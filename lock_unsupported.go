//go:build !windows && !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

// SPDX-License-Identifier: Apache-2.0

package client

import (
	"fmt"
	"os"
	"path/filepath"
)

// acquireHostLock reports that the host-exclusive lock is not implemented on
// this platform.
func acquireHostLock(dir string) (*os.File, error) {
	return nil, fmt.Errorf("client store: host-exclusive lock is not supported on this platform: %s", filepath.Join(dir, lockFileName))
}
