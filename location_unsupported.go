//go:build !windows

// SPDX-License-Identifier: Apache-2.0

package client

// checkLocationPlatform reports that storage-location validation is only
// implemented on Windows. On other platforms the required volume and network
// checks are not available, so Open must not pretend a location is supported.
func checkLocationPlatform(dir string) error {
	return &LocationError{Path: dir, Reason: "location validation is not supported on this platform"}
}
