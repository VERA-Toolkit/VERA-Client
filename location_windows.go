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
// UNC/network form, temporary directory, then the volume type of the path
// root. It rejects only clearly unsupported locations and does not certify
// durability. Reparse points (junctions, symlinks, cloud redirects) are
// deliberately not inspected: they are not, by themselves, evidence of a
// network or temporary location.
func checkLocationPlatform(dir string) error {
	if isNetworkPath(dir) {
		return &LocationError{Path: dir, Reason: "network path"}
	}
	if isTempPath(dir) {
		return &LocationError{Path: dir, Reason: "temporary/unsupported location"}
	}
	root, ok := volumeRoot(dir)
	if !ok {
		return &LocationError{Path: dir, Reason: "cannot determine volume type"}
	}
	switch getDriveType(root) {
	case driveFixed, driveRemovable:
		return nil
	case driveRemote:
		return &LocationError{Path: dir, Reason: "network path (mapped network drive)"}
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

// isTempPath reports whether p is the OS temporary directory or a path under
// it. Comparison is case-insensitive because Windows paths are.
func isTempPath(p string) bool {
	temp := filepath.Clean(os.TempDir())
	if temp == "" || temp == "." {
		return false
	}
	if strings.EqualFold(p, temp) {
		return true
	}
	if len(p) > len(temp) && strings.EqualFold(p[:len(temp)], temp) && (p[len(temp)] == '\\' || p[len(temp)] == '/') {
		return true
	}
	return false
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
