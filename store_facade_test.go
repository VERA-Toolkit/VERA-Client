// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"runtime"
	"testing"
)

// testStoreDir creates a clean directory outside the OS temporary directory
// so the storage-location gate accepts it; t.TempDir() is under %TEMP% and is
// rejected by design. The directory is removed by t.Cleanup, and the name
// pattern is gitignored as a backstop.
func testStoreDir(t *testing.T) string {
	t.Helper()
	base, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	dir, err := os.MkdirTemp(base, ".client-store-test-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// requireWindowsStore skips tests that need the Windows-only storage-location
// gate and host-exclusive lock to actually run.
func requireWindowsStore(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("storage-location validation is Windows-specific")
	}
}
