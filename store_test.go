// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// rawExec opens the SQLite file at path with the driver already registered by
// this package, runs each statement, and closes the connection. It is used to
// inject foreign or modified databases without touching the public API.
func rawExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("Exec(%q): %v", stmt, err)
		}
	}
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func TestDefaultDir(t *testing.T) {
	got := DefaultDir()
	if base := os.Getenv("LOCALAPPDATA"); base != "" {
		want := filepath.Join(base, "VERA", "client")
		if got != want {
			t.Fatalf("DefaultDir() = %q, want %q", got, want)
		}
		return
	}
	if !strings.Contains(got, filepath.Join("VERA", "client")) {
		t.Fatalf("DefaultDir() = %q, want a path under VERA/client", got)
	}
}

func TestOpenCloseSingleHost(t *testing.T) {
	dir := t.TempDir()
	foreign := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(foreign, []byte("foreign"), 0o600); err != nil {
		t.Fatalf("WriteFile(foreign): %v", err)
	}

	s, info, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if info.RecoveredUnclean {
		t.Fatalf("fresh store reported unclean reopen: %+v", info)
	}
	if err := s.Put("greeting", []byte("hello")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Close must release only the store's own resources: the database file and
	// foreign files must be untouched, and the lock must be released.
	if _, err := os.Stat(filepath.Join(dir, dbFileName)); err != nil {
		t.Fatalf("database file removed by Close: %v", err)
	}
	if b, err := os.ReadFile(foreign); err != nil || string(b) != "foreign" {
		t.Fatalf("foreign file disturbed: err=%v content=%q", err, b)
	}

	s2, _, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after close failed, lock not released: %v", err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestDualHostExclusion(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("host-exclusive CreateFileW(share=0) is Windows-specific")
	}
	dir := t.TempDir()
	s, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	// A real second process attempts to open the same store directory while
	// this process still holds host.lock. It must be denied by the exclusive
	// file handle, not by a named mutex.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperOpenStore$")
	cmd.Env = append(os.Environ(), "CLIENT_TEST_HELPER_DIR="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper process failed: %v\n%s", err, out)
	}
	text := string(out)
	if !strings.Contains(text, "OPEN_ERR") {
		t.Fatalf("second process was not denied; helper output:\n%s", text)
	}
	if !strings.Contains(text, "CreateFileW(share=0)") {
		t.Fatalf("error does not name the failing call; helper output:\n%s", text)
	}
	if !strings.Contains(text, "code 32") {
		t.Fatalf("error does not carry the Windows sharing-violation code; helper output:\n%s", text)
	}
}

func TestHelperOpenStore(t *testing.T) {
	dir := os.Getenv("CLIENT_TEST_HELPER_DIR")
	if dir == "" {
		return
	}
	_, _, err := Open(dir)
	if err != nil {
		fmt.Printf("OPEN_ERR: %v\n", err)
		return
	}
	fmt.Println("OPEN_OK")
}

func TestReopenAfterCleanCloseReadsData(t *testing.T) {
	dir := t.TempDir()
	s, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Put("name", []byte("vera")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, info, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if info.RecoveredUnclean {
		t.Fatalf("clean close reported as unclean: %+v", info)
	}
	v, ok := s2.Get("name")
	if !ok || string(v) != "vera" {
		t.Fatalf("existing data not read after reopen: ok=%v value=%q", ok, v)
	}
}

func TestReopenAfterCrashRecognizesUnclean(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "helper.ready")

	// A helper process opens the store, commits a write, and is then
	// force-killed without Close. This is evidence for a process crash, not
	// power loss; the committed row must survive the crash.
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperOpenPutAndHold$")
	cmd.Env = append(os.Environ(),
		"CLIENT_TEST_HELPER_DIR="+dir,
		"CLIENT_TEST_HELPER_READY="+ready,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	waitForFile(t, ready, 15*time.Second)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()

	s, info, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer s.Close()
	if !info.RecoveredUnclean {
		t.Fatalf("expected RecoveredUnclean after crash, got %+v", info)
	}
	v, ok := s.Get("name")
	if !ok || string(v) != "vera" {
		t.Fatalf("committed data lost after crash: ok=%v value=%q", ok, v)
	}
}

func TestHelperOpenPutAndHold(t *testing.T) {
	dir := os.Getenv("CLIENT_TEST_HELPER_DIR")
	if dir == "" {
		return
	}
	ready := os.Getenv("CLIENT_TEST_HELPER_READY")
	s, _, err := Open(dir)
	if err != nil {
		fmt.Printf("OPEN_ERR: %v\n", err)
		return
	}
	if err := s.Put("name", []byte("vera")); err != nil {
		fmt.Printf("PUT_ERR: %v\n", err)
		return
	}
	if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
		fmt.Printf("READY_ERR: %v\n", err)
		return
	}
	fmt.Println("READY")
	// Block without ever closing the store. A sleep loop keeps a pending
	// timer so the Go runtime does not report a goroutine deadlock while the
	// parent force-kills this process.
	for {
		time.Sleep(time.Hour)
	}
}

func TestUncommittedRolledBackAfterCrash(t *testing.T) {
	dir := t.TempDir()

	// Phase 1: commit one row and close cleanly.
	s, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Put("committed", []byte("yes")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Phase 2: a helper opens the store, begins a transaction, inserts a row,
	// and is force-killed before Commit. The uncommitted half must not remain.
	ready := filepath.Join(dir, "helper.ready")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperUncommittedAndHold$")
	cmd.Env = append(os.Environ(),
		"CLIENT_TEST_HELPER_DIR="+dir,
		"CLIENT_TEST_HELPER_READY="+ready,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	waitForFile(t, ready, 15*time.Second)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()

	s2, info, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer s2.Close()
	if !info.RecoveredUnclean {
		t.Fatalf("expected RecoveredUnclean after crash, got %+v", info)
	}
	if v, ok := s2.Get("committed"); !ok || string(v) != "yes" {
		t.Fatalf("committed row lost: ok=%v value=%q", ok, v)
	}
	if _, ok := s2.Get("uncommitted"); ok {
		t.Fatalf("uncommitted row survived the crash")
	}
}

func TestHelperUncommittedAndHold(t *testing.T) {
	dir := os.Getenv("CLIENT_TEST_HELPER_DIR")
	if dir == "" {
		return
	}
	ready := os.Getenv("CLIENT_TEST_HELPER_READY")
	s, _, err := Open(dir)
	if err != nil {
		fmt.Printf("OPEN_ERR: %v\n", err)
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		fmt.Printf("BEGIN_ERR: %v\n", err)
		return
	}
	if _, err := tx.Exec("INSERT INTO entries(key, value) VALUES(?, ?)", "uncommitted", []byte("no")); err != nil {
		fmt.Printf("INSERT_ERR: %v\n", err)
		return
	}
	if err := os.WriteFile(ready, []byte("ready"), 0o600); err != nil {
		fmt.Printf("READY_ERR: %v\n", err)
		return
	}
	fmt.Println("READY")
	// Killed before Commit; the open transaction must be rolled back by SQLite
	// recovery on the next open.
	for {
		time.Sleep(time.Hour)
	}
}

func TestIncompatibleFormatRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, dbFileName)
	if err := os.WriteFile(path, []byte("this is not a sqlite database"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read injected file: %v", err)
	}

	_, _, err = Open(dir)
	if !errors.Is(err, ErrIncompatibleFormat) {
		t.Fatalf("expected ErrIncompatibleFormat, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after reject: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("file was modified or repaired on format rejection")
	}
}

func TestForeignApplicationIDRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, dbFileName)
	// A valid SQLite database that is not ours: application_id is left 0.
	rawExec(t, path, "CREATE TABLE t(x)")

	_, _, err := Open(dir)
	if !errors.Is(err, ErrIncompatibleFormat) {
		t.Fatalf("expected ErrIncompatibleFormat, got %v", err)
	}
}

func TestIncompatibleVersionRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, dbFileName)
	// Our application_id but an unsupported schema version.
	rawExec(t, path,
		fmt.Sprintf("PRAGMA application_id=%d", storeAppID),
		"PRAGMA user_version=99",
	)

	_, _, err := Open(dir)
	if !errors.Is(err, ErrIncompatibleVersion) {
		t.Fatalf("expected ErrIncompatibleVersion, got %v", err)
	}
}

func TestWriteFailureLeavesOldDataIntact(t *testing.T) {
	dir := t.TempDir()
	s, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if err := s.Put("keep", []byte("old")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Simulated disk-full injection: SQLite's own max_page_count limit is
	// lowered so the next growth fails with SQLITE_FULL. This is a simulation,
	// not a real quota/volume fault.
	if _, err := s.db.Exec("PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatalf("journal_mode=DELETE: %v", err)
	}
	if _, err := s.db.Exec("PRAGMA max_page_count=2"); err != nil {
		t.Fatalf("max_page_count: %v", err)
	}

	big := make([]byte, 1<<20)
	err = s.Put("big", big)
	if !errors.Is(err, ErrDiskFull) {
		t.Fatalf("expected ErrDiskFull, got %v", err)
	}

	if _, ok := s.Get("big"); ok {
		t.Fatalf("failed write left the new row behind")
	}
	if v, ok := s.Get("keep"); !ok || string(v) != "old" {
		t.Fatalf("old data lost after failed write: ok=%v value=%q", ok, v)
	}
}

func TestCorruptionRejectedNoRebuild(t *testing.T) {
	dir := t.TempDir()
	s, _, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var pageSize int
	if err := s.db.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		t.Fatalf("page_size: %v", err)
	}
	if err := s.Put("keep", []byte("old")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	path := filepath.Join(dir, dbFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read database file: %v", err)
	}
	if len(b) <= pageSize {
		t.Fatalf("database has %d bytes, want more than one page (%d) to corrupt", len(b), pageSize)
	}
	corrupted := append([]byte(nil), b...)
	// Flip the page-type byte at the start of the second page. This breaks
	// the page structure that SQLite's integrity_check validates.
	corrupted[pageSize] ^= 0xFF
	if err := os.WriteFile(path, corrupted, 0o600); err != nil {
		t.Fatalf("write corrupted file: %v", err)
	}

	_, _, err = Open(dir)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read after corruption reject: %v", err)
	}
	if !bytes.Equal(after, corrupted) {
		t.Fatalf("corrupted database was silently rebuilt, repaired or cleared")
	}
	if len(after) == 0 {
		t.Fatalf("corrupted database was emptied")
	}
}
