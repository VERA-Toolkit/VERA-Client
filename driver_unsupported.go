//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !illumos

// SPDX-License-Identifier: Apache-2.0

package client

// classifyDBError is a no-op fallback for platforms where the SQLite driver is
// not available. Open fails earlier with a "driver unavailable" error on those
// platforms, so this path is only reachable defensively.
func classifyDBError(err error) error { return err }
