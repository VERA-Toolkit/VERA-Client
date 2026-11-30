//go:build windows

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// Drive types reported by GetDriveTypeW (winbase.h).
const (
	driveUnknown   = 0
	driveNoRootDir = 1
	driveRemovable = 2
	driveFixed     = 3
	driveRemote    = 4
	driveCDROM     = 5
	driveRAMDisk   = 6
)

var (
	kernel32DLL       = syscall.NewLazyDLL("kernel32.dll")
	procGetDriveTypeW = kernel32DLL.NewProc("GetDriveTypeW")
)

// checkLocationPlatform applies the conservative Windows checks, in order:
// UNC/network form, temporary directory, known cloud-sync directory, then the
// volume type of the path root. It rejects clearly unsupported or unverified
// locations and does not certify durability. Reparse points (junctions,
// symlinks, cloud redirects) are deliberately not inspected: they are not, by
// themselves, evidence of a network or temporary location.
func checkLocationPlatform(dir string) error {
	if isNetworkPath(dir) {
		return &LocationError{Path: dir, Reason: "network path"}
	}
	if isTempPath(dir) {
		return &LocationError{Path: dir, Reason: "temporary/unsupported location"}
	}
	if isCloudSyncPath(dir) {
		return &LocationError{Path: dir, Reason: "cloud-synced directory"}
	}
	root, ok := volumeRoot(dir)
	if !ok {
		return &LocationError{Path: dir, Reason: "cannot determine volume type"}
	}
	return locationForDriveType(dir, getDriveType(root))
}

// locationForDriveType maps a GetDriveTypeW result to a pass or a rejection.
// It is separated from the syscall so the decision table can be tested without
// attaching removable or virtual media.
func locationForDriveType(dir string, dt uint32) error {
	switch dt {
	case driveFixed:
		return nil
	case driveRemote:
		return &LocationError{Path: dir, Reason: "network path (mapped network drive)"}
	case driveRemovable:
		return &LocationError{Path: dir, Reason: "removable drive (durability and locking not verified)"}
	case driveRAMDisk:
		return &LocationError{Path: dir, Reason: "ram disk or virtual drive"}
	case driveCDROM:
		return &LocationError{Path: dir, Reason: "read-only optical media"}
	default:
		return &LocationError{Path: dir, Reason: "cannot determine volume type"}
	}
}

// isNetworkPath reports a Windows UNC path (\\server\share\...). filepath.Abs
// preserves UNC paths and normalizes a leading //server/share into backslash
// form, so a backslash-prefix check is sufficient after Abs.
func isNetworkPath(p string) bool {
	return len(p) >= 2 && p[0] == '\\' && p[1] == '\\'
}

// cloudSyncEnvVars are the config-path variables of known sync providers. The
// list is deliberately minimal; it does not claim to cover every sync product.
var cloudSyncEnvVars = []string{"OneDrive", "OneDriveConsumer", "OneDriveCommercial"}

// isTempPath reports whether p is the OS temporary directory or a path under
// it.
func isTempPath(p string) bool {
	return pathWithin(os.TempDir(), p)
}

// isCloudSyncPath reports whether p is under a configured sync-provider path.
// The check only reads environment variables and compares paths; it creates
// nothing and does not probe the filesystem.
func isCloudSyncPath(p string) bool {
	for _, name := range cloudSyncEnvVars {
		if base := os.Getenv(name); base != "" && pathWithin(base, p) {
			return true
		}
	}
	return false
}

// pathWithin reports whether p equals base or is a descendant of base.
// Comparison is case-insensitive because Windows paths are.
func pathWithin(base, p string) bool {
	base = filepath.Clean(base)
	if base == "" || base == "." {
		return false
	}
	if strings.EqualFold(p, base) {
		return true
	}
	return len(p) > len(base) && strings.EqualFold(p[:len(base)], base) && (p[len(base)] == '\\' || p[len(base)] == '/')
}

// volumeRoot returns the root path GetDriveTypeW understands ("C:\" for a
// drive-letter path). UNC paths are rejected earlier by isNetworkPath.
func volumeRoot(p string) (string, bool) {
	if len(p) >= 2 && p[1] == ':' {
		return p[:2] + "\\", true
	}
	return "", false
}

// getDriveType calls GetDriveTypeW through the standard library only; it adds
// no third-party dependency. A call failure or an undeterminable type is
// reported as driveUnknown.
func getDriveType(root string) uint32 {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return driveUnknown
	}
	r, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}
