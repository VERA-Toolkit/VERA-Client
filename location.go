// SPDX-License-Identifier: Apache-2.0

package client

import (
	"errors"
	"fmt"
)

// ErrUnsupportedLocation is the sentinel for every storage-location
// rejection. It is a domain error: the path is not an acceptable home for the
// active store, so Open must not create the directory, the lock file or the
// database there.
var ErrUnsupportedLocation = errors.New("client store: storage location is not supported")

// LocationError reports why a path was rejected as an unsupported storage
// location. Reason distinguishes network paths, temporary directories,
// virtual or ram disks, and locations whose volume type cannot be determined.
type LocationError struct {
	Path   string
	Reason string
}

func (e *LocationError) Error() string {
	return fmt.Sprintf("client store: unsupported storage location %s: %s", e.Path, e.Reason)
}

// Unwrap makes LocationError match ErrUnsupportedLocation for errors.Is.
func (e *LocationError) Unwrap() error { return ErrUnsupportedLocation }

// validateLocation reports whether dir may host the active store. It is the
// single gate that every platform-specific check must pass through before
// Open creates anything. A nil result is not a durability guarantee; it only
// means the path passed the conservative checks implemented on this platform.
func validateLocation(dir string) error {
	return checkLocationPlatform(dir)
}
